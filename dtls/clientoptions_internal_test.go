package dtls

import (
	"crypto/x509"
	"fmt"
	"math"
	"testing"

	piondtls "github.com/pion/dtls/v3"
	piondtlsv4 "github.com/pion/dtls/v4"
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

func TestDTLSClientOptionsNilVerifyCallback(t *testing.T) {
	peer := func([][]byte, [][]*x509.Certificate) error { return nil }
	conn := func(*piondtls.State) error { return nil }

	o := NewDTLSClientOptions().WithVerifyPeerCertificate(peer)
	require.True(t, o.hasVerifyCallback())
	require.NoError(t, o.err)

	// A nil callback clears its own kind and records an error that Dial
	// returns, so failing closed does not depend on pion.
	o = o.WithVerifyPeerCertificate(nil)
	require.False(t, o.hasVerifyCallback())
	require.ErrorIs(t, o.err, errNilVerifyPeerCertificate)
	require.ErrorIs(t, clientConfigError(o), errNilVerifyPeerCertificate)
	_, err := newClientConn(nil, o, "localhost", 0)
	require.ErrorIs(t, err, errNilVerifyPeerCertificate)

	// The other kind keeps the delegation, but the error stays.
	o = NewDTLSClientOptions().WithVerifyConnection(conn).WithVerifyPeerCertificate(nil)
	require.True(t, o.hasVerifyCallback())
	require.ErrorIs(t, o.err, errNilVerifyPeerCertificate)

	// A later non-nil callback does not clear the error.
	o = NewDTLSClientOptions().WithVerifyConnection(nil).WithVerifyConnection(conn)
	require.True(t, o.hasVerifyCallback())
	require.ErrorIs(t, o.err, errNilVerifyConnection)
}

func TestNewDTLSv4ClientOptionsCopiesOptions(t *testing.T) {
	mtu := piondtlsv4.WithMTU(1200)
	serverName := piondtlsv4.WithServerName("example")
	skip := piondtlsv4.WithInsecureSkipVerify(true)

	tests := []struct {
		name string
		opts []piondtlsv4.ClientOption
	}{
		{name: "nilSlice", opts: nil},
		{name: "emptySlice", opts: []piondtlsv4.ClientOption{}},
		{name: "one", opts: []piondtlsv4.ClientOption{mtu}},
		{name: "many", opts: []piondtlsv4.ClientOption{mtu, serverName, skip}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			want := append([]piondtlsv4.ClientOption(nil), tt.opts...)
			o := NewDTLSv4ClientOptions(tt.opts...)
			for i := range tt.opts {
				tt.opts[i] = nil
			}

			require.Len(t, o.opts, len(want))
			for i := range want {
				// The options are funcs, so compare their identity.
				require.Equal(t, fmt.Sprintf("%p", want[i]), fmt.Sprintf("%p", o.opts[i]),
					"changing the caller's slice must not change the stored options")
			}
			require.False(t, o.skipHostnameVerification)
			require.True(t, o.WithoutHostnameVerification().skipHostnameVerification)
			require.False(t, o.skipHostnameVerification, "WithoutHostnameVerification must not change its receiver")
			require.Equal(t, "named", o.WithServerName("named").serverName)
			require.Empty(t, o.serverName, "WithServerName must not change its receiver")
		})
	}
}

// A datagram may hold several DTLS records, so the buffer grows beyond the size of
// the largest one.
func TestReceiveBufferSize(t *testing.T) {
	require.Equal(t, 1472+2316, receiveBufferSize(1472))
	require.Equal(t, 20000+2316, receiveBufferSize(20000))
	require.Equal(t, maxReceiveBufferSize, receiveBufferSize(math.MaxUint16))
}
