package dtls

import (
	"testing"

	piondtls "github.com/pion/dtls/v3"
	"github.com/stretchr/testify/require"
)

func TestNewDTLSClientOptionsCopiesOptions(t *testing.T) {
	opts := []piondtls.ClientOption{piondtls.WithMTU(1200)}
	o := NewDTLSClientOptions(opts...)
	opts[0] = nil

	require.Len(t, o.opts, 1)
	require.NotNil(t, o.opts[0], "changing the caller's slice must not change the stored options")
}
