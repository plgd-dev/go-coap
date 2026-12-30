package dtls_test

import (
	"context"
	"net"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A datagram larger than the read buffer of the listener does not end it: an
// established session and a new client go on.
func TestServerKeepsServingAfterOversizedDatagram(t *testing.T) {
	psk := func([]byte) ([]byte, error) { return testV4PSKKey, nil }
	clientCfg := &piondtls.Config{
		PSK:             psk,
		PSKIdentityHint: []byte("go-coap client"),
		CipherSuites:    []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
	}
	t.Run("v3 config", func(t *testing.T) {
		l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", clientCfg)
		require.NoError(t, err)
		testOversizedDatagram(t, l, clientCfg)
	})
	t.Run("v3 options", func(t *testing.T) {
		l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", coapNet.NewDTLSServerOptions(
			piondtls.WithPSK(psk),
			piondtls.WithPSKIdentityHint([]byte("go-coap server")),
			piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8),
		))
		require.NoError(t, err)
		testOversizedDatagram(t, l, clientCfg)
	})
	t.Run("v4", func(t *testing.T) {
		l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", v4ServerOptions(append(v4Versions[0].opts, v4PSK())...))
		require.NoError(t, err)
		testOversizedDatagram(t, l, clientCfg)
	})
}

func testOversizedDatagram(t *testing.T, l *coapNet.DTLSListener, clientCfg *piondtls.Config) {
	t.Helper()
	s := dtls.NewServer(options.WithErrors(func(err error) { t.Logf("server: %v", err) }))
	served := make(chan error, 1)
	go func() { served <- s.Serve(l) }()
	defer func() {
		s.Stop()
		assert.NoError(t, <-served)
		assert.NoError(t, l.Close())
	}()

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	established, err := dtls.Dial(l.Addr().String(), clientCfg)
	require.NoError(t, err)
	defer closeClient(t, established)
	require.NoError(t, established.Ping(ctx))

	other, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	defer other.Close()
	// Larger than the read buffer of 8192 bytes, but not than the 9216 bytes
	// that macOS sends by default.
	datagram := make([]byte, 9000)
	n, err := other.WriteTo(datagram, l.Addr())
	require.NoError(t, err)
	require.Len(t, datagram, n)

	require.NoError(t, established.Ping(ctx), "established session")
	created, err := dtls.Dial(l.Addr().String(), clientCfg)
	require.NoError(t, err, "new client")
	defer closeClient(t, created)
	require.NoError(t, created.Ping(ctx), "new client")
}
