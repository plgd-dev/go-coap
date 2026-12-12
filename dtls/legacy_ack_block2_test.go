package dtls_test

import (
	"context"
	"net"
	"strconv"
	"testing"
	"time"

	piondtls "github.com/pion/dtls/v3"
	"github.com/plgd-dev/go-coap/v3/dtls"
	"github.com/plgd-dev/go-coap/v3/internal/testutil/legacyack"
	"github.com/plgd-dev/go-coap/v3/message/pool"
	"github.com/plgd-dev/go-coap/v3/net/blockwise"
	"github.com/plgd-dev/go-coap/v3/options"
	"github.com/plgd-dev/go-coap/v3/udp"
	"github.com/plgd-dev/go-coap/v3/udp/coder"
	"github.com/stretchr/testify/require"
)

// A DTLS client takes WithLegacyACKBlock2Continuation through its UDP client
// config: an ACK carrying the next Block2 request of a Confirmable Block2
// response it sends is served only with the option (RFC 7252 §4.2).
func TestClientLegacyACKBlock2Continuation(t *testing.T) {
	for _, legacy := range []bool{false, true} {
		t.Run("legacy="+strconv.FormatBool(legacy), func(t *testing.T) {
			peerSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			t.Cleanup(func() { _ = peerSocket.Close() })
			clientSocket, err := net.ListenUDP("udp4", &net.UDPAddr{IP: net.IPv4(127, 0, 0, 1)})
			require.NoError(t, err)
			t.Cleanup(func() { _ = clientSocket.Close() })
			psk := piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{0xab, 0xc1, 0x23}, nil })
			identity := piondtls.WithPSKIdentityHint([]byte("identity"))
			cipher := piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_CCM_8)
			peerConn, err := piondtls.ServerWithOptions(peerSocket, clientSocket.LocalAddr(), psk, identity, cipher)
			require.NoError(t, err)
			t.Cleanup(func() { _ = peerConn.Close() })
			clientConn, err := piondtls.ClientWithOptions(clientSocket, peerSocket.LocalAddr(), psk, identity, cipher)
			require.NoError(t, err)
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			handshake := make(chan error, 1)
			go func() { handshake <- peerConn.HandshakeContext(ctx) }()
			require.NoError(t, clientConn.HandshakeContext(ctx))
			require.NoError(t, <-handshake)

			opts := []udp.Option{
				options.WithBlockwise(true, blockwise.SZX1024, legacyack.TransferTimeout),
				options.WithTransmission(1, legacyack.AckTimeout, legacyack.MaxRetransmit),
				options.WithHandlerFunc(legacyack.Handler),
			}
			if legacy {
				opts = append(opts, options.WithLegacyACKBlock2Continuation())
			}
			cc := dtls.Client(clientConn, opts...)
			t.Cleanup(func() { _ = cc.Close() })

			legacyack.Run(t, legacyack.Peer{
				Send: func(data []byte) {
					_, errW := peerConn.Write(data)
					require.NoError(t, errW)
				},
				Read: func(timeout time.Duration) (*pool.Message, error) {
					if errD := peerConn.SetReadDeadline(time.Now().Add(timeout)); errD != nil {
						return nil, errD
					}
					buf := make([]byte, 2048)
					n, errR := peerConn.Read(buf)
					if errR != nil {
						return nil, errR
					}
					m := pool.NewMessage(context.Background())
					_, errU := m.UnmarshalWithDecoder(coder.DefaultCoder, buf[:n])
					return m, errU
				},
			}, legacy)
		})
	}
}
