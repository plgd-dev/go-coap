package net

import (
	"testing"

	piondtls "github.com/pion/dtls/v3"
	"github.com/stretchr/testify/require"
)

func TestNewDTLSServerOptionsCopiesOptions(t *testing.T) {
	opts := []piondtls.ServerOption{piondtls.WithMTU(1200)}
	o := NewDTLSServerOptions(opts...)
	opts[0] = nil

	require.Len(t, o.opts, 1)
	require.NotNil(t, o.opts[0], "changing the caller's slice must not change the stored options")
}
