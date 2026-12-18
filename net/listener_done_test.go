package net_test

import (
	"errors"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	coapNet "github.com/plgd-dev/go-coap/v3/net"
	"github.com/stretchr/testify/require"
)

// Done is closed once the listener is closed, and closing it again is a no-op.
func TestListenerDone(t *testing.T) {
	type listener interface {
		Close() error
		Done() <-chan struct{}
	}
	newListeners := map[string]func(t *testing.T) listener{
		"tcp": func(t *testing.T) listener {
			l, err := coapNet.NewTCPListener("tcp4", "127.0.0.1:0")
			require.NoError(t, err)
			return l
		},
		"tls": func(t *testing.T) listener {
			l, err := coapNet.NewTLSListener("tcp4", "127.0.0.1:0", SetTLSConfig(t))
			require.NoError(t, err)
			return l
		},
		"dtls": func(t *testing.T) listener {
			opts := coapNet.NewDTLSServerOptions(
				piondtls.WithPSK(func([]byte) ([]byte, error) { return []byte{1}, nil }),
				piondtls.WithCipherSuites(piondtls.TLS_PSK_WITH_AES_128_GCM_SHA256),
			)
			l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", opts)
			require.NoError(t, err)
			return l
		},
		"dtls v4": func(t *testing.T) listener {
			opts := coapNet.NewDTLSv4ServerOptions(
				piondtlsv4.WithPSK(nil, func([][]byte) (*piondtlsv4.PSK, error) { return nil, errors.New("unknown identity") }),
			)
			l, err := coapNet.NewDTLSListener("udp4", "127.0.0.1:0", opts)
			require.NoError(t, err)
			return l
		},
	}
	for name, newListener := range newListeners {
		t.Run(name, func(t *testing.T) {
			l := newListener(t)
			select {
			case <-l.Done():
				t.Fatal("Done is closed before the listener")
			default:
			}
			require.NoError(t, l.Close())
			<-l.Done()
			require.NoError(t, l.Close())
		})
	}
}
