package dtls_test

import (
	"bytes"
	"context"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/ciphersuite"
	"github.com/pion/dtls/v4/pkg/protocol"
	"github.com/plgd-dev/go-coap/v3/dtls"
	dtlsServer "github.com/plgd-dev/go-coap/v3/dtls/server"
	"github.com/plgd-dev/go-coap/v3/message"
	"github.com/plgd-dev/go-coap/v3/message/codes"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/net/responsewriter"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp/client"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// v4PSKCCM8 returns the PSK setup that the README, docs/dtls and the examples
// show: a PSK with the OCF cipher suite TLS_PSK_WITH_AES_128_CCM_8 and no
// version pinned.
func v4PSKCCM8(extra ...piondtlsv4.Option) []piondtlsv4.Option {
	return append([]piondtlsv4.Option{
		v4PSK(),
		piondtlsv4.WithCipherSuites(ciphersuite.TLS_PSK_WITH_AES_128_CCM_8),
	}, extra...)
}

// v3PSKCCM8 returns the pion/dtls v3 PSK setup of the deprecated API, with the
// key of v4PSK.
func v3PSKCCM8() []piondtls.Option {
	return []piondtls.Option{
		piondtls.WithPSK(func([]byte) ([]byte, error) { return testV4PSKKey, nil }),
		piondtls.WithPSKIdentityHint([]byte("go-coap server")),
		piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
	}
}

func v3ServerOptions(opts ...piondtls.Option) coapNet.DTLSServerOptions {
	serverOpts := make([]piondtls.ServerOption, 0, len(opts))
	for _, o := range opts {
		serverOpts = append(serverOpts, o)
	}
	return coapNet.NewDTLSServerOptions(serverOpts...)
}

func v3ClientOptions(opts ...piondtls.Option) dtls.DTLSClientOptions {
	clientOpts := make([]piondtls.ClientOption, 0, len(opts))
	for _, o := range opts {
		clientOpts = append(clientOpts, o)
	}
	return dtls.NewDTLSClientOptions(clientOpts...)
}

// serveDTLSAny serves a DTLS listener of any supported configuration until
// the test ends and returns its address.
func serveDTLSAny[T coapNet.DTLSServerConfig](t *testing.T, cfg T, opts ...dtlsServer.Option) string {
	t.Helper()
	l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", cfg)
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

// versionRecorder records the DTLS version that the server negotiated, for a
// pion/dtls/v4 server.
type versionRecorder struct {
	versions chan protocol.Version
}

func newVersionRecorder() *versionRecorder {
	return &versionRecorder{versions: make(chan protocol.Version, 16)}
}

func (r *versionRecorder) onNewConn(cc *client.Conn) {
	if conn, ok := cc.NetConn().(*piondtlsv4.Conn); ok {
		if state, ok := conn.ConnectionState(); ok {
			r.versions <- state.NegotiatedVersion()
		}
	}
}

func contentHandler() dtlsServer.Option {
	return options.WithHandlerFunc(func(w *responsewriter.ResponseWriter[*client.Conn], _ *pool.Message) {
		_ = w.SetResponse(codes.Content, message.TextPlain, bytes.NewReader([]byte("ok")))
	})
}

func getOK(t *testing.T, cc *client.Conn) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), Timeout)
	defer cancel()
	resp, err := cc.Get(ctx, "/")
	require.NoError(t, err)
	require.Equal(t, codes.Content, resp.Code())
}

// clientVersion returns the negotiated DTLS version of a pion/dtls/v4 client.
func clientVersion(t *testing.T, cc *client.Conn) protocol.Version {
	t.Helper()
	conn, ok := cc.NetConn().(*piondtlsv4.Conn)
	require.True(t, ok)
	state, ok := conn.ConnectionState()
	require.True(t, ok)
	return state.NegotiatedVersion()
}

// TestDTLSv4DocumentedPSKSetup runs the PSK setup of the README, docs/dtls
// and the examples (TLS_PSK_WITH_AES_128_CCM_8, no version pinned) on both
// sides. TLS_PSK_WITH_AES_128_CCM_8 is a DTLS 1.2 cipher suite, so the peers
// negotiate DTLS 1.2.
func TestDTLSv4DocumentedPSKSetup(t *testing.T) {
	versions := newVersionRecorder()
	addr := serveDTLSAny(t, v4ServerOptions(v4PSKCCM8()...), contentHandler(), options.WithOnNewConn(versions.onNewConn))
	cc, err := dtls.Dial(addr, v4ClientOptions(v4PSKCCM8()...))
	require.NoError(t, err)
	defer closeClient(t, cc)
	getOK(t, cc)
	require.Equal(t, protocol.Version1_2, clientVersion(t, cc))
	require.Equal(t, protocol.Version1_2, <-versions.versions)
}

// TestDTLSv4ClientServerPinnedTo12 connects an unpinned pion/dtls/v4 client
// to a server that allows only DTLS 1.2, with PSK and with certificates.
func TestDTLSv4ClientServerPinnedTo12(t *testing.T) {
	pin12 := []piondtlsv4.Option{
		piondtlsv4.WithMinVersion(protocol.Version1_2),
		piondtlsv4.WithMaxVersion(protocol.Version1_2),
	}
	t.Run("psk", func(t *testing.T) {
		addr := serveDTLSAny(t, v4ServerOptions(v4PSKCCM8(pin12...)...), contentHandler())
		cc, err := dtls.Dial(addr, v4ClientOptions(v4PSKCCM8()...))
		require.NoError(t, err)
		defer closeClient(t, cc)
		getOK(t, cc)
		require.Equal(t, protocol.Version1_2, clientVersion(t, cc))
	})
	t.Run("pki", func(t *testing.T) {
		serverOpts, clientOpts, _ := createDTLSv4PKIOptions(t,
			piondtlsv4.WithMinVersion(protocol.Version1_2),
			piondtlsv4.WithMaxVersion(protocol.Version1_2))
		addr := serveDTLSAny(t, serverOpts, contentHandler())
		cc, err := dtls.Dial(addr, clientOpts)
		require.NoError(t, err)
		defer closeClient(t, cc)
		getOK(t, cc)
		require.Equal(t, protocol.Version1_2, clientVersion(t, cc))
	})
}

// TestDTLSv4DefaultPKINegotiates13 checks that two pion/dtls/v4 peers with
// certificates and no version options negotiate DTLS 1.3.
func TestDTLSv4DefaultPKINegotiates13(t *testing.T) {
	serverOpts, clientOpts, _ := createDTLSv4PKIOptions(t)
	versions := newVersionRecorder()
	addr := serveDTLSAny(t, serverOpts, contentHandler(), options.WithOnNewConn(versions.onNewConn))
	cc, err := dtls.Dial(addr, clientOpts)
	require.NoError(t, err)
	defer closeClient(t, cc)
	getOK(t, cc)
	require.Equal(t, protocol.Version1_3, clientVersion(t, cc))
	require.Equal(t, protocol.Version1_3, <-versions.versions)
}

// TestDTLSv4InteropWithV3 connects go-coap peers of the two pion/dtls majors:
// a pion/dtls/v4 client to a pion/dtls v3 server and a pion/dtls v3 client to
// a pion/dtls/v4 server, over DTLS 1.2 with the documented PSK setup.
func TestDTLSv4InteropWithV3(t *testing.T) {
	t.Run("v4 client, v3 server", func(t *testing.T) {
		addr := serveDTLSAny(t, v3ServerOptions(v3PSKCCM8()...), contentHandler())
		cc, err := dtls.Dial(addr, v4ClientOptions(v4PSKCCM8()...))
		require.NoError(t, err)
		defer closeClient(t, cc)
		getOK(t, cc)
		require.Equal(t, protocol.Version1_2, clientVersion(t, cc))
	})
	t.Run("v3 client, v4 server", func(t *testing.T) {
		versions := newVersionRecorder()
		addr := serveDTLSAny(t, v4ServerOptions(v4PSKCCM8()...), contentHandler(), options.WithOnNewConn(versions.onNewConn))
		cc, err := dtls.Dial(addr, v3ClientOptions(v3PSKCCM8()...))
		require.NoError(t, err)
		defer closeClient(t, cc)
		getOK(t, cc)
		require.IsType(t, &piondtls.Conn{}, cc.NetConn())
		require.Equal(t, protocol.Version1_2, <-versions.versions)
	})
}
