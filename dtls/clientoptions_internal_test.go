package dtls

import (
	"fmt"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	"github.com/stretchr/testify/require"
)

func TestNewDTLSClientOptionsCopiesOptions(t *testing.T) {
	mtu := piondtls.WithMTU(1200)
	serverName := piondtls.WithServerName("example")
	psk := piondtls.WithPSKIdentityHint([]byte("hint"))

	// Distinct identities make a change of order visible.
	require.NotEqual(t, fmt.Sprintf("%p", mtu), fmt.Sprintf("%p", serverName))
	require.NotEqual(t, fmt.Sprintf("%p", serverName), fmt.Sprintf("%p", psk))

	tests := []struct {
		name string
		opts []piondtls.ClientOption
	}{
		{name: "nilSlice", opts: nil},
		{name: "emptySlice", opts: []piondtls.ClientOption{}},
		{name: "one", opts: []piondtls.ClientOption{mtu}},
		{name: "many", opts: []piondtls.ClientOption{mtu, serverName, psk}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := append([]piondtls.ClientOption(nil), tt.opts...)
			o := NewDTLSClientOptions(tt.opts...)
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
