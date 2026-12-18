package tcp

import (
	"crypto/tls"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestTLSClientConfig(t *testing.T) {
	const host = "example.com"
	// The ServerName is derived from the target as crypto/tls.Dialer derives it.
	for _, tt := range []struct {
		target string
		want   string
	}{
		{target: host + ":5684", want: host},
		{target: "127.0.0.1:5684", want: "127.0.0.1"},
		{target: "[::1]:5684", want: "[::1]"},
		{target: host, want: host},
	} {
		t.Run(tt.target, func(t *testing.T) {
			cfg := &tls.Config{MinVersion: tls.VersionTLS12}
			got := tlsClientConfig(cfg, tt.target)
			require.Equal(t, tt.want, got.ServerName)
			require.Equal(t, uint16(tls.VersionTLS12), got.MinVersion)
			require.NotSame(t, cfg, got)
			require.Empty(t, cfg.ServerName, "the configuration of the caller is not changed")
		})
	}

	cfg := &tls.Config{ServerName: "coap.example", MinVersion: tls.VersionTLS12}
	require.Same(t, cfg, tlsClientConfig(cfg, "192.0.2.1:5684"), "a ServerName that is set is kept")
}
