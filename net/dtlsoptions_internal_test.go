package net

import (
	"fmt"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
	"github.com/stretchr/testify/require"
)

func TestNewDTLSServerOptionsCopiesOptions(t *testing.T) {
	mtu := piondtls.WithMTU(1200)
	serverName := piondtls.WithServerName("example")
	psk := piondtls.WithPSKIdentityHint([]byte("hint"))

	// Distinct identities make a change of order visible.
	require.NotEqual(t, fmt.Sprintf("%p", mtu), fmt.Sprintf("%p", serverName))
	require.NotEqual(t, fmt.Sprintf("%p", serverName), fmt.Sprintf("%p", psk))

	tests := []struct {
		name string
		opts []piondtls.ServerOption
	}{
		{name: "nilSlice", opts: nil},
		{name: "emptySlice", opts: []piondtls.ServerOption{}},
		{name: "one", opts: []piondtls.ServerOption{mtu}},
		{name: "many", opts: []piondtls.ServerOption{mtu, serverName, psk}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := append([]piondtls.ServerOption(nil), tt.opts...)
			o := NewDTLSServerOptions(tt.opts...)
			for i := range tt.opts {
				tt.opts[i] = nil
			}

			require.Len(t, o.opts, len(want))
			for i := range want {
				// The options are funcs, so compare their identity.
				require.Equal(t, fmt.Sprintf("%p", want[i]), fmt.Sprintf("%p", o.opts[i]),
					"changing the caller's slice must not change the stored options")
			}
		})
	}
}

func TestNewDTLSv4ServerOptionsCopiesOptions(t *testing.T) {
	mtu := piondtlsv4.WithMTU(1200)
	serverName := piondtlsv4.WithServerName("example")
	clientAuth := piondtlsv4.WithClientAuth(piondtlsv4.RequireAnyClientCert)

	tests := []struct {
		name string
		opts []piondtlsv4.ServerOption
	}{
		{name: "nilSlice", opts: nil},
		{name: "emptySlice", opts: []piondtlsv4.ServerOption{}},
		{name: "one", opts: []piondtlsv4.ServerOption{mtu}},
		{name: "many", opts: []piondtlsv4.ServerOption{mtu, serverName, clientAuth}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := append([]piondtlsv4.ServerOption(nil), tt.opts...)
			o := NewDTLSv4ServerOptions(tt.opts...)
			for i := range tt.opts {
				tt.opts[i] = nil
			}

			require.Len(t, o.opts, len(want))
			for i := range want {
				// The options are funcs, so compare their identity.
				require.Equal(t, fmt.Sprintf("%p", want[i]), fmt.Sprintf("%p", o.opts[i]),
					"changing the caller's slice must not change the stored options")
			}
		})
	}
}
