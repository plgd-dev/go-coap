package net

import (
	"net"
	"os"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/pion/dtls/v4/pkg/crypto/selfsign"
	"github.com/stretchr/testify/require"
)

// sendFromLoopback sends datagram from a new socket to the port of to at dst,
// and returns the address of the socket.
func sendFromLoopback(t *testing.T, dst net.IP, to net.Addr, datagram []byte) (net.Addr, error) {
	t.Helper()
	peer, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	t.Cleanup(func() { _ = peer.Close() })
	_, err = peer.WriteToUDP(datagram, &net.UDPAddr{IP: dst, Port: to.(*net.UDPAddr).Port})
	return peer.LocalAddr(), err
}

// TestDTLSListenerIgnoresDatagramsSentToGroup checks that a listener begins no
// connection for a datagram sent to a broadcast address.
func TestDTLSListenerIgnoresDatagramsSentToGroup(t *testing.T) {
	loopbackBroadcast := net.IPv4(127, 255, 255, 255)
	probe, err := net.ListenUDP("udp4", nil)
	require.NoError(t, err)
	defer func() { _ = probe.Close() }()
	require.NoError(t, probe.SetReadDeadline(time.Now().Add(time.Second)))
	if _, err = sendFromLoopback(t, loopbackBroadcast, probe.LocalAddr(), []byte{0}); err == nil {
		_, err = probe.Read(make([]byte, 1))
	}
	if err != nil {
		if os.Getenv("GO_COAP_REQUIRE_BROADCAST") != "" {
			t.Fatalf("loopback broadcast required, but unavailable: %v", err)
		}
		t.Skipf("loopback broadcast unavailable: %v", err)
	}

	cert, err := selfsign.GenerateSelfSigned()
	require.NoError(t, err)
	// One handshake record that holds an empty fragment of a ClientHello.
	record := append([]byte{22, 0xfe, 0xfd, 0, 0, 0, 0, 0, 0, 0, 0, 0, 12, 1}, make([]byte, 11)...)
	for _, tt := range []struct {
		name   string
		listen func(network string) (*DTLSListener, error)
	}{
		{"pion v4", func(network string) (*DTLSListener, error) {
			return NewDTLSListener(network, ":0", NewDTLSv4ServerOptions(piondtlsv4.WithCertificates(cert)))
		}},
		{"pion v3 options", func(network string) (*DTLSListener, error) {
			return NewDTLSListener(network, ":0", NewDTLSServerOptions(piondtls.WithCertificates(cert)))
		}},
		{"pion v3 listen config", func(network string) (*DTLSListener, error) {
			return NewDTLSListener(network, ":0", NewDTLSServerOptions(piondtls.WithCertificates(cert), piondtls.WithListenConfig(net.ListenConfig{})))
		}},
		{"pion v3 config", func(network string) (*DTLSListener, error) {
			return NewDTLSListener(network, ":0", &piondtls.Config{ //nolint:staticcheck // the deprecated configuration is still supported
				PSK:          func([]byte) ([]byte, error) { return []byte{1}, nil },
				CipherSuites: []piondtls.CipherSuiteID{piondtls.TLS_PSK_WITH_AES_128_CCM_8},
			})
		}},
	} {
		for _, network := range []string{udpNetwork, "udp4"} {
			t.Run(tt.name+"/"+network, func(t *testing.T) {
				l, errL := tt.listen(network)
				require.NoError(t, errL)
				defer func() { _ = l.Close() }()
				_, errL = sendFromLoopback(t, loopbackBroadcast, l.Addr(), record)
				require.NoError(t, errL)
				// An address of the host that no interface has.
				unicastPeer, errL := sendFromLoopback(t, net.IPv4(127, 0, 0, 2), l.Addr(), record)
				require.NoError(t, errL)

				conn, errL := l.Accept()
				require.NoError(t, errL)
				defer func() { _ = conn.Close() }()
				require.Equal(t, unicastPeer.String(), conn.RemoteAddr().String())
			})
		}
	}
}

// TestDTLSv4ListenerClosesSocketOnInvalidOptions checks that the address can be
// used again after a listener failed because of its options.
func TestDTLSv4ListenerClosesSocketOnInvalidOptions(t *testing.T) {
	probe, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
	require.NoError(t, err)
	addr := probe.LocalAddr().String()
	require.NoError(t, probe.Close())
	_, err = NewDTLSListener("udp4", addr, NewDTLSv4ServerOptions(piondtlsv4.WithMTU(-1)))
	require.Error(t, err)
	again, err := net.ListenPacket("udp4", addr)
	require.NoError(t, err)
	require.NoError(t, again.Close())
}
